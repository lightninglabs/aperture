package proxy

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/freebie"
	"github.com/lightninglabs/aperture/pricer"
)

var (
	filePrefix       = "!file"
	filePrefixHex    = filePrefix + "+hex"
	filePrefixBase64 = filePrefix + "+base64"

	// headerEnvRefRegexp matches ${NAME} environment references in header
	// values. Only the braced form is recognized, so literal dollar signs
	// in header values keep working.
	headerEnvRefRegexp = regexp.MustCompile(
		`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`,
	)
)

const (
	// defaultServicePrice is price in satoshis to be used as the default
	// service price.
	defaultServicePrice = 1

	// maxServicePrice is the maximum price in satoshis that can be used
	// to create an invoice through lnd.
	maxServicePrice = btcutil.SatoshiPerBitcoin * 100000

	// protocolHTTPS is the protocol of a service whose backend is reached
	// over TLS.
	protocolHTTPS = "https"
)

// RewriteConfig defines what should be rewritten in a proxied client request.
type RewriteConfig struct {
	// Prefix is an absolute path that is prepended to the request path
	// before forwarding to the backend service.
	Prefix string `long:"prefix" description:"Absolute path prefix to prepend to the request path"`
}

// Service generically specifies configuration data for backend services to the
// Aperture proxy.
type Service struct {
	// Name is the name of the L402-enabled service. It must not contain a
	// slash; see ValidateServiceName.
	Name string `long:"name" description:"Name of the L402-enabled service"`

	// TLSCertPath is the optional path to the service's TLS certificate.
	// A backend whose certificate is not signed by a system root, such as
	// a self-signed one, is verified against it. The certificate is
	// trusted for every https service with this service's address, and
	// not for other addresses. The file is read again when the backend's
	// certificate fails to verify, so a replaced certificate is trusted
	// without a restart.
	TLSCertPath string `long:"tlscertpath" description:"Path to the service's TLS certificate, to verify a backend that is not signed by a system root"`

	// TLSSkipVerify turns off verification of the backend's certificate.
	// Anyone on the path to the backend can then read and change what is
	// sent to it, so it is for local testing only. It is only valid for an
	// https service, and only takes effect if every https service at the
	// address sets it.
	TLSSkipVerify bool `long:"tlsskipverify" description:"Do not verify the backend's TLS certificate. For local testing only"`

	// TLSServerName is the name the backend's certificate is verified
	// for, and sent as the TLS server name, instead of the host in
	// Address. It is for a backend reached by a name or IP that its
	// certificate does not cover. A service at the same address that does
	// not set one takes it. It is only valid for an https service, and
	// cannot be set with TLSSkipVerify.
	TLSServerName string `long:"tlsservername" description:"Name to verify the backend's TLS certificate for, instead of the host in the address"`

	// Address is the service's IP address and port.
	Address string `long:"address" description:"service instance rpc address"`

	// Protocol is the protocol that should be used to connect to the
	// service. Currently supported is http and https.
	Protocol string `long:"protocol" description:"service instance protocol"`

	// Auth is the authentication level required for this service to be
	// accessed. Valid values are "on" for full authentication, "freebie X"
	// for X free requests per IP address before authentication is required
	// or "off" for no authentication.
	Auth auth.Level `long:"auth" description:"required authentication"`

	// AuthScheme specifies which payment authentication scheme(s) to use
	// for this service. Valid values are "l402", "mpp", or "l402+mpp". An
	// empty value offers and accepts every enabled scheme, which is only
	// L402 unless MPP is enabled.
	AuthScheme string `long:"authscheme" description:"Payment auth scheme: l402, mpp, or l402+mpp"`

	// HostRegexp is a regular expression that is tested against the 'Host'
	// HTTP header field to find out if this service should be used.
	HostRegexp string `long:"hostregexp" description:"Regular expression to match the host against"`

	// PathRegexp is a regular expression that is tested against the path
	// of the URL of a request to find out if this service should be used.
	PathRegexp string `long:"pathregexp" description:"Regular expression to match the path of the URL against"`

	// Headers is a map of strings that defines header name and values that
	// should always be passed to the backend service, overwriting any
	// headers with the same name that might have been set by the client
	// request.
	// If the value of a header field starts with the prefix "!file+hex:",
	// the rest of the value is treated as a path to a file and the content
	// of that file is sent to the backend with each call (hex encoded).
	// If the value starts with the prefix "!file+base64:", the content of
	// the file is sent encoded as base64.
	// References of the form ${NAME} are replaced with the value of the
	// environment variable NAME at startup, so secrets like upstream API
	// keys can stay out of the config file (e.g. "Bearer ${UPSTREAM_KEY}").
	// A reference to an unset or empty variable fails startup.
	Headers map[string]string `long:"headers" description:"Header fields to always pass to the service"`

	// Timeout is an optional value that indicates in how many seconds the
	// service's caveat should time out relative to the time of creation. So
	// if a value of 100 is set, then the timeout will be 100 seconds
	// after creation of the L402.
	Timeout int64 `long:"timeout" description:"An integer value that indicates the number of seconds until the service access expires"`

	// Capabilities is the list of capabilities authorized for the service
	// at the base tier.
	Capabilities string `long:"capabilities" description:"A comma-separated list of the service capabilities authorized for the base tier"`

	// Constraints is the set of constraints that will take form of caveats.
	// They'll be enforced for a service at the base tier. The key should
	// correspond to the caveat's condition.
	Constraints map[string]string `long:"constraints" description:"The service constraints to enforce at the base tier"`

	// Price is the custom L402 value in satoshis to be used for the
	// service's endpoint.
	Price int64 `long:"price" description:"Static L402 value in satoshis to be used for this service"`

	// DynamicPrice holds the config options needed for initialising
	// the pricer if a gPRC server is to be used for price data.
	DynamicPrice pricer.Config `long:"dynamicprice" description:"Configuration for connecting to the gRPC server to use for the pricer backend"`

	// AuthWhitelistPaths is an optional list of regular expressions that
	// are matched against the path of the URL of a request. If the request
	// URL matches, L402 authentication is checked but not required. Failed
	// authentication removes Authorization and both macaroon headers before
	// forwarding. Grpc-Metadata-Authorization is always removed when auth is
	// enabled. Explicit service-level Auth "off" bypasses these checks.
	// E.g. the path for a gRPC call looks like this:
	// /package_name.ServiceName/MethodName
	AuthWhitelistPaths []string `long:"authwhitelistpaths" description:"List of regular expressions for paths that don't require authentication'"`

	// AuthSkipInvoiceCreationPaths is an optional list of regular
	// expressions that are matched against the path of the URL of a
	// request. If the request URL matches any of those regular
	// expressions, the call will not try to create an invoice for the
	// request, but still try to do the l402 authentication.
	AuthSkipInvoiceCreationPaths []string `long:"authskipinvoicecreationpaths" description:"List of regular expressions for paths that will skip invoice creation'"`

	// RateLimits is an optional list of rate-limiting rules for this
	// service. Each rule specifies a path pattern and rate limit
	// parameters. All matching rules are evaluated; if any rule denies
	// the request, it is rejected.
	RateLimits []*RateLimitConfig `long:"ratelimits" description:"List of rate limiting rules for this service"`

	// Rewrite defines what should be rewritten in the client request.
	Rewrite RewriteConfig `long:"rewrite" description:"Values to rewrite in the client request"`

	// compiledHostRegexp is the compiled host regex.
	compiledHostRegexp *regexp.Regexp

	// compiledPathRegexp is the compiled path regex.
	compiledPathRegexp *regexp.Regexp

	// compiledAuthWhitelistPaths is the compiled auth whitelist paths.
	compiledAuthWhitelistPaths []*regexp.Regexp

	// compiledAuthSkipInvoiceCreationPaths is the compiled auth skip
	// invoice creation paths.
	compiledAuthSkipInvoiceCreationPaths []*regexp.Regexp

	freebieDB   freebie.DB
	pricer      pricer.Pricer
	rateLimiter *RateLimiter
}

// prepareRewrite validates and normalizes the rewrite configuration.
func (s *Service) prepareRewrite() error {
	if s.Rewrite.Prefix == "" {
		return nil
	}

	u, err := url.Parse(s.Rewrite.Prefix)
	if err != nil {
		return fmt.Errorf("invalid prefix format: %v", err)
	}
	if u.Host != "" || u.Scheme != "" || u.Path == "" || u.Path[0] != '/' ||
		u.RawQuery != "" || u.Fragment != "" {

		return fmt.Errorf("invalid prefix format: expected absolute "+
			"path, got %q", u)
	}

	// Store the prefix as-is since it's already validated as an absolute
	// path. The rewrite function will use it directly without redundant
	// re-encoding via EscapedPath().
	s.Rewrite.Prefix = u.Path

	return nil
}

// ResourceName returns the string to be used to identify which resource a
// macaroon has access to. If DynamicPrice Enabled option is set to true then
// the service has further restrictions per resource and so the name will
// include both the service name and the specific resource name. Otherwise
// authorisation is only restricted by service name.
func (s *Service) ResourceName(resourcePath string) string {
	if s.DynamicPrice.Enabled {
		return fmt.Sprintf("%s%s", s.Name, resourcePath)
	}

	return s.Name
}

// ValidateServiceName checks that a service name cannot collide with the
// per-resource token namespace of another service. ResourceName appends the
// request path to the name of a dynamic-price service, so a name containing a
// slash could overlap the names another service issues tokens under.
//
// A caveat splits its condition from its value at the first '=', and a
// capabilities caveat carries the service name in its condition, so a name
// containing one could not be read back by the backend that checks it. The
// timeout caveat names the token instead, whose own name may end in the
// request path, so the mint checks that one when it is configured.
func ValidateServiceName(name string) error {
	if strings.Contains(name, "/") {
		return fmt.Errorf("invalid service name %q, must not contain "+
			"'/'", name)
	}
	if strings.Contains(name, "=") {
		return fmt.Errorf("invalid service name %q, must not contain "+
			"'='", name)
	}

	return nil
}

// AuthRequired determines the auth level required for a given request.
func (s *Service) AuthRequired(r *http.Request) auth.Level {
	// Does the request match any whitelist entry?
	for _, pathRegexp := range s.compiledAuthWhitelistPaths {
		if pathRegexp.MatchString(r.URL.Path) {
			log.Tracef("Req path [%s] matches whitelist entry "+
				"[%s].", r.URL.Path, pathRegexp)
			return auth.LevelOff
		}
	}

	// By default we always return the service level auth setting.
	return s.Auth
}

// SkipInvoiceCreation determines if an invoice should be created for a
// given request.
func (s *Service) SkipInvoiceCreation(r *http.Request) bool {
	for _, pathRegexp := range s.compiledAuthSkipInvoiceCreationPaths {
		if pathRegexp.MatchString(r.URL.Path) {
			log.Tracef("Req path [%s] matches skip  entry "+
				"[%s].", r.URL.Path, pathRegexp)
			return true
		}
	}

	return false
}

// cloneServices copies the given services along with the parts of them that
// prepareServices rewrites, so that preparing the copies leaves the originals
// untouched.
func cloneServices(services []*Service) []*Service {
	clones := make([]*Service, len(services))
	for i, service := range services {
		clone := *service
		clone.Headers = maps.Clone(service.Headers)

		clone.RateLimits = make(
			[]*RateLimitConfig, len(service.RateLimits),
		)
		for j, rateLimit := range service.RateLimits {
			rateLimitClone := *rateLimit
			clone.RateLimits[j] = &rateLimitClone
		}

		clones[i] = &clone
	}

	return clones
}

// prepareServices prepares the backend service configurations to be used by the
// proxy.
//
//nolint:gocyclo
func prepareServices(services []*Service) error {
	// Check the TLS options of all services before any is prepared, so a
	// refused set leaves nothing open, such as a dynamic pricer's client.
	if err := validateBackendTLS(services); err != nil {
		return err
	}

	for _, service := range services {
		if err := ValidateServiceName(service.Name); err != nil {
			return err
		}

		authLevel, err := auth.ParseLevel(string(service.Auth))
		if err != nil {
			return fmt.Errorf("service %q: %w", service.Name, err)
		}

		service.Auth = authLevel

		// Schemes match by substring, so a value outside this set
		// could match the wrong authenticators, or none, and every
		// challenge for the service would fail.
		scheme := strings.ToLower(service.AuthScheme)
		switch scheme {
		case "", auth.AuthSchemeL402, auth.AuthSchemeMPP,
			auth.AuthSchemeL402MPP:

			service.AuthScheme = scheme

		default:
			return fmt.Errorf("service %q: invalid authscheme %q, "+
				"want %s, %s or %s", service.Name,
				service.AuthScheme, auth.AuthSchemeL402,
				auth.AuthSchemeMPP, auth.AuthSchemeL402MPP)
		}

		// Each freebie enabled service gets its own store.
		if service.Auth.IsFreebie() {
			service.freebieDB = freebie.NewMemIPMaskStore(
				service.Auth.FreebieCount(),
			)
		}

		// Replace placeholders/directives in the header fields with the
		// actual desired values. Environment references are expanded
		// first, so a file directive's path may itself carry one.
		for key, value := range service.Headers {
			value, err := expandHeaderEnv(value)
			if err != nil {
				return err
			}
			service.Headers[key] = value

			if !strings.HasPrefix(value, filePrefix) {
				continue
			}

			parts := strings.Split(value, ":")
			if len(parts) != 2 {
				return fmt.Errorf("invalid header config, " +
					"must be '!file+hex:path'")
			}
			prefix, fileName := parts[0], parts[1]
			bytes, err := os.ReadFile(fileName)
			if err != nil {
				return err
			}

			// There are two supported formats to encode the file
			// content in: hex and base64.
			switch prefix {
			case filePrefixHex:
				newValue := hex.EncodeToString(bytes)
				service.Headers[key] = newValue

			case filePrefixBase64:
				newValue := base64.StdEncoding.EncodeToString(
					bytes,
				)
				service.Headers[key] = newValue

			default:
				return fmt.Errorf("unsupported file prefix "+
					"format %s", value)
			}
		}

		err = service.prepareRewrite()
		if err != nil {
			return err
		}

		// Compile the host regex.
		compiledHostRegexp, err := regexp.Compile(service.HostRegexp)
		if err != nil {
			return fmt.Errorf("error compiling host regex: %w", err)
		}
		service.compiledHostRegexp = compiledHostRegexp

		// Compile the path regex.
		if service.PathRegexp != "" {
			compiledPathRegexp, err := regexp.Compile(
				service.PathRegexp,
			)
			if err != nil {
				return fmt.Errorf("error compiling path "+
					"regex: %w", err)
			}
			service.compiledPathRegexp = compiledPathRegexp
		}

		service.compiledAuthWhitelistPaths = make(
			[]*regexp.Regexp, 0, len(service.AuthWhitelistPaths),
		)

		// Make sure all whitelist regular expression entries actually
		// compile so we run into an eventual panic during startup and
		// not only when the request happens.
		for _, entry := range service.AuthWhitelistPaths {
			regExp, err := regexp.Compile(entry)
			if err != nil {
				return fmt.Errorf("error validating auth "+
					"whitelist: %w", err)
			}
			service.compiledAuthWhitelistPaths = append(
				service.compiledAuthWhitelistPaths, regExp,
			)
		}

		service.compiledAuthSkipInvoiceCreationPaths = make(
			[]*regexp.Regexp, 0, len(
				service.AuthSkipInvoiceCreationPaths,
			),
		)

		// Make sure all skip invoice creation regular expression
		// entries actually compile so we run into an eventual panic
		// during startup and not only when the request happens.
		for _, entry := range service.AuthSkipInvoiceCreationPaths {
			regExp, err := regexp.Compile(entry)
			if err != nil {
				return fmt.Errorf("error validating skip "+
					"invoice creation whitelist: %w", err)
			}
			service.compiledAuthSkipInvoiceCreationPaths = append(
				service.compiledAuthSkipInvoiceCreationPaths,
				regExp,
			)
		}

		// Validate and compile rate limit configurations.
		if len(service.RateLimits) > 0 {
			for i, rl := range service.RateLimits {
				// Validate required fields.
				if rl.Requests <= 0 {
					return fmt.Errorf("service %s rate "+
						"limit %d: requests must be "+
						"positive", service.Name, i)
				}
				if rl.Per <= 0 {
					return fmt.Errorf("service %s rate "+
						"limit %d: per duration must "+
						"be positive", service.Name, i)
				}

				// Compile path regex if provided.
				if rl.PathRegexp != "" {
					compiled, err := regexp.Compile(
						rl.PathRegexp,
					)
					if err != nil {
						return fmt.Errorf("service %s "+
							"rate limit %d: error "+
							"compiling path regex: "+
							"%w", service.Name, i,
							err)
					}
					rl.compiledPathRegexp = compiled
				}
			}

			// Create the rate limiter for this service.
			service.rateLimiter = NewRateLimiter(
				service.Name, service.RateLimits,
			)

			log.Infof("Initialized rate limiter for service %s "+
				"with %d rules", service.Name,
				len(service.RateLimits))
		}

		// Validate the dynamic pricer configuration, which also catches
		// a metered-but-disabled misconfiguration that would silently
		// turn metering off.
		if err := service.DynamicPrice.Validate(); err != nil {
			return fmt.Errorf("service %s dynamic price config: %w",
				service.Name, err)
		}

		// If dynamic prices are enabled then use the provided
		// DynamicPrice options to initialise a gRPC backed
		// pricer client.
		if service.DynamicPrice.Enabled {
			priceClient, err := pricer.NewGRPCPricer(
				&service.DynamicPrice,
			)
			if err != nil {
				return fmt.Errorf("error initializing "+
					"pricer: %v", err)
			}

			service.pricer = priceClient
			continue
		}

		// Check that the price for the service is not negative and not
		// more than the maximum amount allowed by lnd. If no price, or
		// a price of zero satoshis, is set the then default price of 1
		// satoshi is to be used.
		switch {
		case service.Price == 0:
			log.Debugf("Using default L402 price of %v satoshis for "+
				"service %s.", defaultServicePrice, service.Name)
			service.Price = defaultServicePrice
		case service.Price < 0:
			return fmt.Errorf("negative price set for "+
				"service %s", service.Name)
		case service.Price > maxServicePrice:
			return fmt.Errorf("maximum price exceeded for "+
				"service %s", service.Name)
		}

		// Initialise a default pricer where all resources in a server
		// are given the same price.
		service.pricer = pricer.NewDefaultPricer(service.Price)
	}
	return nil
}

// HasBackendTLSOptions reports whether the service sets any option for the TLS
// connection to its backend. The admin API can neither show nor set them.
func (s *Service) HasBackendTLSOptions() bool {
	return s.TLSCertPath != "" || s.TLSSkipVerify || s.TLSServerName != ""
}

// ValidateBackendTLSChange checks a change of the services of a running proxy,
// such as one made through the admin API, before it is applied. On top of the
// checks UpdateServices makes, it refuses a change that leaves services with
// and without tlsskipverify at one https backend address. The certificate of
// such an address is verified, so the change would turn verification back on
// for the services that turned it off. An address that already had both
// before the change is not refused, so that it does not block other changes.
// It also refuses a change that takes the tlscertpath or tlsservername of an
// https backend address away from the https services still there.
func ValidateBackendTLSChange(current, updated []*Service) error {
	if err := validateBackendTLS(updated); err != nil {
		return err
	}

	before := mixedSkipVerify(current)
	after := mixedSkipVerify(updated)
	for _, service := range httpsServices(updated) {
		mix, ok := after[service.Address]
		if !ok {
			continue
		}
		if _, ok := before[service.Address]; ok {
			continue
		}

		return fmt.Errorf("services %q set tlsskipverify for the "+
			"backend %v and services %q do not: the services of "+
			"an address must all set it or all not", mix.skipped,
			service.Address, mix.verified)
	}

	return validateTLSOptionsKept(current, updated)
}

// addressTLS holds which https services of one backend address set each TLS
// option.
type addressTLS struct {
	// services are the https services at the address.
	services []string

	// certPaths are the services that set tlscertpath.
	certPaths []string

	// serverNames are the services that set tlsservername.
	serverNames []string
}

// httpsAddressTLS returns, by address, which https services of each backend
// address set each TLS option.
func httpsAddressTLS(services []*Service) map[string]*addressTLS {
	byAddress := make(map[string]*addressTLS)
	for _, service := range httpsServices(services) {
		opts, ok := byAddress[service.Address]
		if !ok {
			opts = &addressTLS{}
			byAddress[service.Address] = opts
		}

		opts.services = append(opts.services, service.Name)
		if service.TLSCertPath != "" {
			opts.certPaths = append(opts.certPaths, service.Name)
		}
		if service.TLSServerName != "" {
			opts.serverNames = append(
				opts.serverNames, service.Name,
			)
		}
	}

	return byAddress
}

// validateTLSOptionsKept refuses a change that takes the TLS options of an
// https backend address away from the https services still there. A service
// uses the tlscertpath of every https service at its address, and takes the
// address's tlsservername if it sets none, so a service created through the
// admin API, which cannot set either, may use those of a config service.
// Deleting that service, or switching it to http, would leave the others with
// a backend they no longer trust.
func validateTLSOptionsKept(current, updated []*Service) error {
	before := httpsAddressTLS(current)
	after := httpsAddressTLS(updated)
	for _, address := range slices.Sorted(maps.Keys(before)) {
		was, now := before[address], after[address]
		if now == nil {
			continue
		}

		if len(was.certPaths) > 0 && len(now.certPaths) == 0 {
			return fmt.Errorf("services %q at the https backend "+
				"%v use the tlscertpath of services %q: "+
				"change or delete them first", now.services,
				address, was.certPaths)
		}

		if len(was.serverNames) > 0 && len(now.serverNames) == 0 {
			return fmt.Errorf("services %q at the https backend "+
				"%v use the tlsservername of services %q: "+
				"change or delete them first", now.services,
				address, was.serverNames)
		}
	}

	return nil
}

// validateServerNames checks that the https services of one backend address do
// not set different tlsservernames. A request is sent to an address, not to a
// service, so an address has one name its certificate is verified for. A
// service without a name takes the name of its address. That lets a service
// created through the admin API, which cannot set a name, share the address of
// a config service that does.
func validateServerNames(services []*Service) error {
	byAddress := make(map[string]*Service)
	for _, service := range httpsServices(services) {
		if service.TLSServerName == "" {
			continue
		}

		other, ok := byAddress[service.Address]
		if !ok {
			byAddress[service.Address] = service

			continue
		}

		if other.TLSServerName != service.TLSServerName {
			return fmt.Errorf("services %q and %q have the "+
				"address %v but a different tlsservername",
				other.Name, service.Name, service.Address)
		}
	}

	return nil
}

// validateBackendTLS checks the options for the TLS connection to the backend
// of each service.
func validateBackendTLS(services []*Service) error {
	for _, service := range services {
		if service.TLSSkipVerify && service.Protocol != protocolHTTPS {
			return fmt.Errorf("service %q: tlsskipverify is only "+
				"valid with protocol https", service.Name)
		}

		if service.TLSServerName != "" &&
			service.Protocol != protocolHTTPS {

			return fmt.Errorf("service %q: tlsservername is only "+
				"valid with protocol https", service.Name)
		}

		if service.TLSSkipVerify && service.TLSServerName != "" {
			return fmt.Errorf("service %q: tlsservername and "+
				"tlsskipverify cannot both be set",
				service.Name)
		}
	}

	return validateServerNames(services)
}

// expandHeaderEnv replaces ${NAME} environment references in a header value
// with the variable's value. A reference to an unset or empty variable is an
// error rather than an empty substitution, so a missing secret fails startup
// instead of silently sending a malformed header upstream.
func expandHeaderEnv(value string) (string, error) {
	var expandErr error
	expanded := headerEnvRefRegexp.ReplaceAllStringFunc(
		value, func(ref string) string {
			// Strip the ${ and } delimiters around the name.
			name := ref[2 : len(ref)-1]

			envValue, ok := os.LookupEnv(name)
			if !ok || envValue == "" {
				expandErr = fmt.Errorf("environment variable "+
					"%s referenced in a service header is "+
					"not set", name)
			}

			return envValue
		},
	)
	if expandErr != nil {
		return "", expandErr
	}

	return expanded, nil
}

package konnectivityproxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/armon/go-socks5"
	"github.com/go-logr/logr"
	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/proxy"
)

// The ProxyDialer is the dialer used to connect via a Konnectivity proxy
// It implements the ContextDialer and Dialer interfaces as well as a
// the socks5.NameResolver interface to look up names through the konnectivity
// tunnel if necessary.
type ProxyDialer interface {
	proxy.ContextDialer
	proxy.Dialer
	socks5.NameResolver
	IsCloudAPI(string) bool
}

// Options specifies the inputs for creating a Konnectivity dialer.
type Options struct {
	// CAFile or CABytes specifies the CA bundle that should be used to verify
	// connections to the Konnectivity server. One or the other can be specified,
	// not both. REQUIRED.
	CAFile  string
	CABytes []byte

	// ClientCertFile or ClientCertBytes specifies the client certificate to be used
	// to authenticate to the Konnectivity server (via mTLS). One or the other can
	// be specified, not both. REQUIRED.
	ClientCertFile  string
	ClientCertBytes []byte

	// ClientKeyFile or ClientKeyBytes specifies the client key to be used to
	// authenticate to the Konnectivity server (via mTLS). One or the other can be
	// specified, not both. REQUIRED.
	ClientKeyFile  string
	ClientKeyBytes []byte

	// KonnectivityHost is the host name of the Konnectivity server proxy. REQUIRED.
	KonnectivityHost string

	// KonnectivityPort is the port of the Konnectivity server proxy. REQUIRED.
	KonnectivityPort uint32

	// ConnectDirectlyToCloudAPIs specifies whether cloud APIs should be bypassed
	// by the proxy. This is used by the ingress operator to be able to create DNS records
	// before worker nodes are present in the cluster.
	// See https://github.com/openshift/hypershift/pull/1601
	ConnectDirectlyToCloudAPIs bool

	// ExcludeCloudAPIHosts is a list of hostnames to exclude when determining if a particular
	// hostname is a CloudAPI hostname.
	// This is needed in the case when we use an internal proxy whose hostname ends in
	// one of the cloud API suffixes we check. We should not need to use the management cluster
	// proxy to get to the endpoint.
	ExcludeCloudAPIHosts []string

	// ResolveFromManagementClusterDNS tells the dialer to fallback to the management
	// cluster's DNS (and direct dialer) initially until the konnectivity tunnel is available.
	// Once the konnectivity tunnel is available, it no longer falls back on the management
	// cluster. This is used by the OAuth server to allow quicker initialization of identity
	// providers while worker nodes have not joined.
	// See https://github.com/openshift/hypershift/pull/2261
	ResolveFromManagementClusterDNS bool

	// ResolveFromGuestClusterDNS tells the dialer to resolve names using the guest
	// cluster's coreDNS service. Used by oauth and ingress operator.
	ResolveFromGuestClusterDNS bool

	// ResolveBeforeDial tells the dialer to resolve names before creating a TCP connection
	// through the Konnectivity server. This is needed by the HTTPS konnectivity proxy since the
	// hostname to be proxied needs to be resolved before being sent to the user's proxy.
	ResolveBeforeDial bool

	// DisableResolver disables any name resolution by the resolver. This is used by the CNO.
	// See https://github.com/openshift/hypershift/pull/3986
	DisableResolver bool

	// PreferIPv4 filters DNS results to IPv4 when the data plane is single-stack IPv4.
	PreferIPv4 bool

	// Client for the hosted cluster. This is used by the resolver to resolve names either via
	// service name or via coredns. REQUIRED (unless DisableResolver is specified)
	Client client.Client

	// Log is the logger to use for the dialer. No log output is generated if not specified.
	Log logr.Logger
}

func (o *Options) Validate() error {
	var errs []error
	if len(o.CAFile) > 0 && len(o.CABytes) > 0 {
		errs = append(errs, fmt.Errorf("cannot specify both CAFile and CABytes"))
	}
	if len(o.CAFile) == 0 && len(o.CABytes) == 0 {
		errs = append(errs, fmt.Errorf("CAFile or CABytes is required"))
	}
	if len(o.ClientCertFile) > 0 && len(o.ClientCertBytes) > 0 {
		errs = append(errs, fmt.Errorf("cannot specify both ClientCertFile and ClientCertBytes"))
	}
	if len(o.ClientCertFile) == 0 && len(o.ClientCertBytes) == 0 {
		errs = append(errs, fmt.Errorf("ClientCertFile or ClientCertBytes is required"))
	}
	if len(o.ClientKeyFile) > 0 && len(o.ClientKeyBytes) > 0 {
		errs = append(errs, fmt.Errorf("cannot specify both ClientKeyFile and ClientKeyBytes"))
	}
	if len(o.ClientKeyFile) == 0 && len(o.ClientKeyBytes) == 0 {
		errs = append(errs, fmt.Errorf("ClientKeyFile or ClientKeyBytes is required"))
	}

	if len(o.KonnectivityHost) == 0 {
		errs = append(errs, fmt.Errorf("KonnectivityHost is required"))
	}
	if o.KonnectivityPort == 0 {
		errs = append(errs, fmt.Errorf("KonnectivityPort is required"))
	}

	if !o.DisableResolver && o.Client == nil {
		errs = append(errs, fmt.Errorf("client is required when resolving names"))
	}

	return errors.NewAggregate(errs)
}

func readFileOrBytes(name string, b []byte) ([]byte, error) {
	if len(b) > 0 {
		return b, nil
	}
	result, err := os.ReadFile(name)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", name, err)
	}
	return result, nil
}

// NewKonnectivityDialer creates a dialer that uses a konnectivity server as a
// tunnel to obtain a TCP connection to the target address. The dialer also includes
// a resolver that optionally uses the same konnectivity server to resolve names
// via the CoreDNS service in a hosted cluster.
func NewKonnectivityDialer(opts Options) (ProxyDialer, error) {
	if err := opts.Validate(); err != nil {
		return nil, fmt.Errorf("failed validation: %w", err)
	}

	var caBytes, clientCertBytes, clientKeyBytes []byte
	var err error

	caBytes, err = readFileOrBytes(opts.CAFile, opts.CABytes)
	if err != nil {
		return nil, err
	}
	clientCertBytes, err = readFileOrBytes(opts.ClientCertFile, opts.ClientCertBytes)
	if err != nil {
		return nil, err
	}
	clientKeyBytes, err = readFileOrBytes(opts.ClientKeyFile, opts.ClientKeyBytes)
	if err != nil {
		return nil, err
	}

	proxy := &konnectivityProxy{
		ca:                              caBytes,
		clientCert:                      clientCertBytes,
		clientKey:                       clientKeyBytes,
		konnectivityHost:                opts.KonnectivityHost,
		konnectivityPort:                opts.KonnectivityPort,
		connectDirectlyToCloudAPIs:      opts.ConnectDirectlyToCloudAPIs,
		resolveFromManagementClusterDNS: opts.ResolveFromManagementClusterDNS,
		resolveBeforeDial:               opts.ResolveBeforeDial,
		excludeCloudHosts:               sets.New(opts.ExcludeCloudAPIHosts...),
	}
	proxy.proxyResolver = proxyResolver{
		client:                       opts.Client,
		disableResolver:              opts.DisableResolver,
		resolveFromGuestCluster:      opts.ResolveFromGuestClusterDNS,
		resolveFromManagementCluster: opts.ResolveFromManagementClusterDNS,
		mustResolve:                  opts.ResolveBeforeDial,
		preferIPv4:                   opts.PreferIPv4,
		konnectivityHealth:           newKonnectivityHealth(),
		log:                          opts.Log,
		isCloudAPI:                   proxy.IsCloudAPI,
	}
	proxy.proxyResolver.guestClusterResolver = &guestClusterResolver{
		client:               opts.Client,
		konnectivityDialFunc: proxy.DialContext,
		preferIPv4:           opts.PreferIPv4,
		log:                  opts.Log,
	}
	return proxy, nil
}

// konnectivityProxy is the implementation of the ProxyDialer interface
type konnectivityProxy struct {
	ca                              []byte
	clientCert                      []byte
	clientKey                       []byte
	konnectivityHost                string
	konnectivityPort                uint32
	connectDirectlyToCloudAPIs      bool
	resolveFromManagementClusterDNS bool
	resolveBeforeDial               bool

	proxyResolver

	tlsConfigOnce sync.Once
	tlsConfig     *tls.Config

	httpDialerOnce sync.Once
	httpDialer     proxy.Dialer
	httpProxyFunc  func(*url.URL) (*url.URL, error)

	excludeCloudHosts sets.Set[string]
}

func (p *konnectivityProxy) Dial(network, address string) (net.Conn, error) {
	return p.DialContext(context.Background(), network, address)
}

func (p *konnectivityProxy) getTLSConfig() *tls.Config {
	p.tlsConfigOnce.Do(func() {
		certPool := x509.NewCertPool()
		if !certPool.AppendCertsFromPEM(p.ca) {
			panic("cannot load client CA")
		}
		p.tlsConfig = &tls.Config{
			RootCAs:    certPool,
			MinVersion: tls.VersionTLS12,
		}
		cert, err := tls.X509KeyPair(p.clientCert, p.clientKey)
		if err != nil {
			panic(fmt.Sprintf("cannot load client certs: %v", err))
		}
		p.tlsConfig.ServerName = p.konnectivityHost
		p.tlsConfig.Certificates = []tls.Certificate{cert}
	})
	return p.tlsConfig
}

// buildAddressList creates the list of addresses to try, starting with the primary
// address and appending up to maxFallbacks alternative IPs.
func buildAddressList(primaryAddress string, fallbackIPs []net.IP, requestPort string, maxFallbacks int) []string {
	addresses := []string{primaryAddress}
	if len(fallbackIPs) > 0 {
		limit := min(len(fallbackIPs), maxFallbacks)
		for _, ip := range fallbackIPs[:limit] {
			addresses = append(addresses, net.JoinHostPort(ip.String(), requestPort))
		}
	}
	return addresses
}

// DialContext dials the specified address using the specified context. It implements the upstream
// proxy.Dialer interface.
func (p *konnectivityProxy) DialContext(ctx context.Context, network string, requestAddress string) (net.Conn, error) {
	log := p.log.WithName("konnectivityProxy.DialContext")
	log.V(1).Info("Dial called", "network", network, "requestAddress", requestAddress)
	requestHost, requestPort, err := net.SplitHostPort(requestAddress)
	if err != nil {
		return nil, fmt.Errorf("invalid address (%s): %w", requestAddress, err)
	}
	log.V(1).Info("Host and port determined", "requestHost", requestHost, "requestPort", requestPort)
	// return a dial direct function which respects any proxy environment settings
	if p.IsCloudAPI(requestHost) {
		p.log.Info("Host name is cloud API, dialing through mgmt cluster proxy if present")
		return p.dialDirectWithProxy(network, requestAddress)
	}

	// Resolve hostname to IPs when needed (HTTPS proxy path).
	// Resolve() stores fallback IPs in ctx for the loop below.
	tunnelAddress := requestAddress
	if p.resolveBeforeDial && !p.disableResolver && !isIP(requestHost) {
		log.Info("Host name must be resolved before dialing", "host", requestHost)
		var ip net.IP
		ctx, ip, err = p.Resolve(ctx, requestHost)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve name %s: %w", requestHost, err)
		}
		log.Info("Host name resolved", "ip", ip.String())
		tunnelAddress = net.JoinHostPort(ip.String(), requestPort)
	}

	// return a dial direct function ignoring any proxy environment settings
	// Check if konnectivity is unhealthy (based on DNS resolution failures)
	// IMPORTANT: Never bypass konnectivity for DNS connections (port 53), as we need to
	// attempt DNS resolution through konnectivity to check if it has recovered.
	// The DNS server is in the guest cluster and unreachable from management cluster.
	isDNSConnection := requestPort == "53"
	if !isDNSConnection && !p.konnectivityHealth.isHealthy() && p.resolveFromManagementClusterDNS {
		log.Info("Konnectivity is unhealthy, dialing direct via management cluster")
		return p.dialDirectWithoutProxy(ctx, network, requestAddress)
	}

	// Build address list: primary address + any fallback IPs from context.
	// Fallback IPs are populated by Resolve() — either called above (HTTPS)
	// or by the socks5 library before calling DialContext (SOCKS5).
	const maxFallbacks = 3
	addresses := buildAddressList(tunnelAddress, fallbackIPsFromContext(ctx), requestPort, maxFallbacks)
	if len(addresses) > 1 {
		log.Info("Resolved addresses for fallback", "using", len(addresses))
	}

	// Bound total fallback latency so unreachable addresses don't block for minutes.
	// dialThroughKonnectivity derives its CONNECT deadline from this context, so
	// no single attempt can outlive the budget.
	const overallDialBudget = 90 * time.Second
	dialCtx, cancel := context.WithTimeout(ctx, overallDialBudget)
	defer cancel()

	// Try each address through konnectivity, stop on first success.
	var lastErr error
	for i, addr := range addresses {
		if i > 0 {
			log.Info("Retrying with fallback address", "address", addr, "attempt", i+1)
		}
		conn, dialErr := p.dialThroughKonnectivity(dialCtx, addr, requestHost)
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
		log.Info("Connection through konnectivity failed", "address", addr, "err", dialErr)
		if dialCtx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

// dialThroughKonnectivity opens a TLS connection to the konnectivity server and
// sends a CONNECT request to tunnel to the target address.
func (p *konnectivityProxy) dialThroughKonnectivity(ctx context.Context, requestAddress, requestHost string) (net.Conn, error) {
	log := p.log.WithName("konnectivityProxy.dialThroughKonnectivity")
	tlsConfig := p.getTLSConfig()

	konnectivityServerAddress := net.JoinHostPort(p.konnectivityHost, fmt.Sprintf("%d", p.konnectivityPort))
	log.V(1).Info("Dialing konnectivity server", "address", konnectivityServerAddress)
	tlsDialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 60 * time.Second},
		Config:    tlsConfig,
	}
	konnectivityConnection, err := tlsDialer.DialContext(ctx, "tcp", konnectivityServerAddress)
	if err != nil {
		return nil, fmt.Errorf("dialing proxy %q failed: %w", konnectivityServerAddress, err)
	}

	// Bound CONNECT handshake I/O to the earlier of 60s or the context deadline,
	// so the handshake cannot outlive the overallDialBudget set in DialContext.
	connectDeadline := time.Now().Add(60 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(connectDeadline) {
		connectDeadline = d
	}
	_ = konnectivityConnection.SetDeadline(connectDeadline)
	defer func() { _ = konnectivityConnection.SetDeadline(time.Time{}) }()

	connectString := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", requestAddress, requestHost)
	log.V(1).Info("Sending CONNECT to konnectivity server", "target", requestAddress)
	_, err = fmt.Fprintf(konnectivityConnection, "%s", connectString)
	if err != nil {
		log.V(1).Error(err, "Failed to write string to konnectivity server connection")
		_ = konnectivityConnection.Close()
		return nil, err
	}

	br := bufio.NewReader(konnectivityConnection)
	log.V(1).Info("Reading response from konnectivity server")
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		_ = konnectivityConnection.Close()
		return nil, fmt.Errorf("reading HTTP response from CONNECT to %s via proxy %s failed: %w",
			requestAddress, konnectivityServerAddress, err)
	}
	if res.StatusCode != http.StatusOK {
		log.Info("Status code was not 200", "statusCode", res.StatusCode)
		res.Body.Close()
		_ = konnectivityConnection.Close()
		return nil, fmt.Errorf("proxy error from %s while dialing %s: %v", konnectivityServerAddress, requestAddress, res.Status)
	}
	// It's safe to discard the bufio.Reader here and return the original TCP conn directly because we only use this
	// for TLS. In TLS, the client speaks first, so we know there's no unbuffered data, but we can double-check.
	if br.Buffered() > 0 {
		log.Info("The response contained buffered data, none expected")
		res.Body.Close()
		_ = konnectivityConnection.Close()
		return nil, fmt.Errorf("unexpected %d bytes of buffered data from CONNECT proxy %q",
			br.Buffered(), konnectivityServerAddress)
	}
	log.V(1).Info("Successfully created connection through konnectivity")
	return konnectivityConnection, nil
}

// dialDirectWithoutProxy directly connect to the target, ignoring any local proxy settings from the environment
func (p *konnectivityProxy) dialDirectWithoutProxy(ctx context.Context, network, addr string) (net.Conn, error) {
	var d = net.Dialer{
		Timeout: 2 * time.Minute,
	}
	connection, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return connection, nil
}

// dialDirectWithProxy directly connect to the target, respecting any local proxy settings from the environment
func (p *konnectivityProxy) dialDirectWithProxy(network, addr string) (net.Conn, error) {
	p.httpDialerOnce.Do(func() {
		proxyURLStr := os.Getenv("HTTPS_PROXY")
		proxyConfig := &httpproxy.Config{NoProxy: os.Getenv("NO_PROXY")}
		if proxyURLStr != "" {
			proxyURL, err := url.Parse(proxyURLStr)
			if err != nil {
				fmt.Fprintln(os.Stderr, "Failed to parse HTTPS_PROXY")
			} else {
				p.httpDialer = newHTTPDialer(proxyURL)
				proxyConfig.HTTPSProxy = proxyURL.String()
			}
		}
		p.httpProxyFunc = proxyConfig.ProxyFunc()
		if p.httpDialer == nil {
			p.httpDialer = proxy.Direct
		}
	})
	proxyURL, err := p.httpProxyFunc(&url.URL{Scheme: "https", Host: addr})
	if err != nil {
		return nil, fmt.Errorf("failed to select management proxy")
	}
	if proxyURL == nil {
		return proxy.Direct.Dial(network, addr)
	}
	return p.httpDialer.Dial(network, addr)
}

// konnectivityHealth tracks the health of the konnectivity tunnel based on DNS resolution success/failure.
// DNS lookup through konnectivity is used as a health indicator - if it fails, it typically means
// konnectivity is down (usually because there are no workers in the data plane).
type konnectivityHealth struct {
	fallbackToMC    bool          // Whether to fallback to management cluster DNS resolution and direct dialer
	lastFailureTime time.Time     // Time of last DNS resolution failure
	lastRetryTime   time.Time     // Time of last DNS resolution retry
	retryInterval   time.Duration // Interval between DNS resolution retries
	activeRetry     bool          // Whether a retry is currently in progress, prevents multiple simultaneous retries
	mutex           sync.RWMutex  // Mutex to protect the health state
}

func newKonnectivityHealth() *konnectivityHealth {
	return &konnectivityHealth{
		retryInterval: 30 * time.Second, // Retry every 30s
	}
}

// beginRetry determines if a retry attempt should proceed.
// Returns true if the caller should attempt guest DNS resolution.
// Returns false if we're in fallback mode and either:
// - Another goroutine is already retrying, or
// - Not enough time has passed since the last retry
func (kh *konnectivityHealth) beginRetry() bool {
	kh.mutex.Lock()
	defer kh.mutex.Unlock()

	if !kh.fallbackToMC {
		return true // Not in fallback, proceed normally
	}

	if kh.activeRetry {
		return false // Another goroutine is already retrying
	}

	if time.Since(kh.lastRetryTime) < kh.retryInterval {
		return false // Too soon to retry
	}

	kh.activeRetry = true
	kh.lastRetryTime = time.Now()
	return true
}

// endRetry clears the in-progress retry flag regardless of outcome.
func (kh *konnectivityHealth) endRetry() {
	kh.mutex.Lock()
	kh.activeRetry = false
	kh.mutex.Unlock()
}

// markSuccess records that guest DNS succeeded (konnectivity is healthy)
func (kh *konnectivityHealth) markSuccess() {
	kh.mutex.Lock()
	defer kh.mutex.Unlock()
	kh.fallbackToMC = false
	kh.activeRetry = false
}

// markFailure records that guest DNS failed (konnectivity is down)
func (kh *konnectivityHealth) markFailure() {
	kh.mutex.Lock()
	defer kh.mutex.Unlock()
	kh.fallbackToMC = true
	kh.activeRetry = false
	kh.lastFailureTime = time.Now()
	if kh.lastRetryTime.IsZero() {
		kh.lastRetryTime = time.Now()
	}
}

// isHealthy returns whether konnectivity is considered healthy
func (kh *konnectivityHealth) isHealthy() bool {
	kh.mutex.RLock()
	defer kh.mutex.RUnlock()
	return !kh.fallbackToMC
}

// IsCloudAPI is a hardcoded list of domains that should not be routed through Konnectivity but be reached
// through the management cluster. This is needed to support management clusters with a proxy configuration,
// as the components themselves already have proxy env vars pointing to the socks proxy (this binary). If we then
// actually end up proxying or not depends on the env for this binary.
// Cloud API traffic must not depend on the guest cluster: routing it through Konnectivity
// makes it fail as soon as the guest agents are gone (NodePool deletion during cluster
// teardown), which leaves cloud resources behind (see GCP-1532).
// The list is intentionally not scoped to a platform: it only gates on
// connectDirectlyToCloudAPIs, so every cloud API host below is dialed from the
// management cluster regardless of the hosted cluster's platform, matching the
// existing entries (e.g. microsoftonline.com is direct-dialed on AWS clusters too).
// DNS domains. The API list can be found below:
// AWS: https://docs.aws.amazon.com/general/latest/gr/rande.html#regional-endpoints
// AWS ISO: https://docs.aws.amazon.com/general/latest/gr/aws-iso_region.html
// AZURE: https://docs.microsoft.com/en-us/rest/api/azure/#how-to-call-azure-rest-apis-with-curl
// IBMCLOUD: https://cloud.ibm.com/apidocs/iam-identity-token-api#endpoints
// GCP: https://cloud.google.com/apis/docs/overview, e.g. compute/dns/storage/iamcredentials.googleapis.com.
// (accounts.google.com is not listed: the control plane's workload identity
// credential chain only uses sts.googleapis.com and iamcredentials.googleapis.com.)
func (p *konnectivityProxy) IsCloudAPI(host string) bool {
	log := p.log.WithName("konnectivityProxy.IsCloudAPI")
	if !p.connectDirectlyToCloudAPIs {
		// If not connecting directly to cloud APIs, we should not
		// make any distinction between regular hostnames and cloud hostnames.
		// This is used by both the dialer and the resolver in determining how
		// to access cloud api hostnames when connectDirectlyToCloudAPIs is set
		// to true.
		return false
	}
	log.V(1).Info("Determining whether host is cloud API", "host", host)
	if p.excludeCloudHosts.Has(host) {
		log.V(1).Info("Host is in the list of exclude hosts, returning false")
		return false
	}
	if strings.HasSuffix(host, ".amazonaws.com") ||
		strings.HasSuffix(host, ".c2s.ic.gov") ||
		strings.HasSuffix(host, ".hci.ic.gov") ||
		strings.HasSuffix(host, ".sc2s.sgov.gov") ||
		strings.HasSuffix(host, ".microsoftonline.com") ||
		strings.HasSuffix(host, ".azure.com") ||
		strings.HasSuffix(host, ".cloud.ibm.com") ||
		strings.HasSuffix(host, ".googleapis.com") {
		log.V(1).Info("Host has one of the cloud API suffixes, returning true")
		return true
	}
	return false
}

func isIP(address string) bool {
	return net.ParseIP(address) != nil
}
